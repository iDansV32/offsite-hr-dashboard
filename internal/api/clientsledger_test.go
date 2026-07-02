package api_test

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// flagRoutes is the canonical M4.3 route inventory used by both
// the default-on enabled smoke and the explicit-false kill-
// switch test. Kept as one declaration so the two tests can't
// drift apart.
func flagRoutes() []struct {
	method, path string
	body         string
} {
	id := uuid.New().String()
	return []struct{ method, path, body string }{
		{"GET", "/api/clients", ""},
		{"POST", "/api/clients", `{"name":"x"}`},
		{"GET", "/api/clients/" + id, ""},
		{"POST", "/api/clients/" + id + "/contacts", `{"name":"x"}`},
		{"POST", "/api/clients/" + id + "/events", `{"name":"e","timingText":"t"}`},
		{"GET", "/api/events/" + id, ""},
		{"POST", "/api/events/" + id + "/offers", `{}`},
		// Commit D — send-offer route.
		{"POST", "/api/events/" + id + "/offers/" + uuid.New().String() + "/send", ""},
		// Commit E — assignment + contractor surface routes.
		{"POST", "/api/events/" + id + "/assignments", `{"contractorId":"` + uuid.New().String() + `"}`},
		{"GET", "/api/me/client-events", ""},
		{"GET", "/api/me/client-events/" + id, ""},
		// Commit F — ledger append.
		{"POST", "/api/events/" + id + "/ledger", `{"field":"estimated_headcount","newValue":"30"}`},
	}
}

// TestM4Clients_FlagGate_DefaultOn: with M4_CLIENTS_ENABLED
// unset, the lead's list endpoint returns 200 with an empty
// clients array. Same for the contractor's client-events list.
// These two endpoints are the cleanest signal of default-on
// behavior: the flag gate is the only mechanism that could
// produce a 404 on a list-style read against an empty fixture
// (RLS produces an empty list, not 404, when there are no
// matching rows).
//
// We don't iterate every route here — the kill-switch test
// already pins per-route flag-deny shape, and the rest of the
// test suite covers per-route behavior on the happy path with
// `t.Setenv("M4_CLIENTS_ENABLED", "true")` (still valid post-G
// because "true" is not "false"; default-on accepts any non-
// false value).
func TestM4Clients_FlagGate_DefaultOn(t *testing.T) {
	// Explicitly NOT setting M4_CLIENTS_ENABLED — verifying the
	// default-on behavior introduced in commit G.
	srv, fx := newTestServer(t)

	// Lead-side list: 200 with empty array.
	resp := rawRequest(t, srv, "GET", "/api/clients", fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("default-on lead list: got %d, want 200; body=%s", resp.StatusCode, body)
	}

	// Contractor-side list: 200 with empty array for a fresh
	// contractor with no assignments.
	resp2 := rawRequest(t, srv, "GET", "/api/me/client-events", fx.contractorA, nil)
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("default-on contractor list: got %d, want 200; body=%s", resp2.StatusCode, body)
	}
}

// TestM4Clients_FlagGate_ExplicitFalseDisables: when the env var
// is explicitly set to "false" (case-insensitive), every M4.3
// route returns uniform 404 with the canonical not_found
// envelope. This is the kill-switch contract: operators set
// `M4_CLIENTS_ENABLED=false` to disable the surface without a
// code change, and the wire shape is byte-identical to the
// original dark-by-default response.
func TestM4Clients_FlagGate_ExplicitFalseDisables(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "false")
	srv, fx := newTestServer(t)
	for _, r := range flagRoutes() {
		t.Run(r.method+r.path, func(t *testing.T) {
			var body []byte
			if r.body != "" {
				body = []byte(r.body)
			}
			resp := rawRequest(t, srv, r.method, r.path, fx.lead1, body)
			defer resp.Body.Close()
			if resp.StatusCode != 404 {
				t.Errorf("kill switch, %s %s: got status %d, want 404", r.method, r.path, resp.StatusCode)
			}
			data, _ := io.ReadAll(resp.Body)
			if !strings.Contains(string(data), `"code":"not_found"`) {
				t.Errorf("kill switch, %s %s: body=%s (want uniform not_found shape)", r.method, r.path, data)
			}
		})
	}
}

// TestM4Clients_FlagGate_CaseInsensitive: confirms the flag
// parses "FALSE", "False", "false" identically, and that other
// values (typos, empty) leave the surface enabled. This is the
// fail-OPEN contract: a misconfigured env var shouldn't
// silently take the product surface offline.
func TestM4Clients_FlagGate_CaseInsensitive(t *testing.T) {
	cases := []struct {
		envValue string
		enabled  bool
	}{
		{"", true},         // unset / empty → enabled
		{"true", true},     // historical opt-in value still works → enabled
		{"TRUE", true},     // capital → enabled
		{"false", false},   // explicit lower → disabled
		{"FALSE", false},   // explicit upper → disabled
		{"False", false},   // mixed case → disabled
		{" false ", false}, // padded — TrimSpace before comparison
		{"ture", true},     // typo → enabled (fail-open)
		{"1", true},        // common bool-y value, but not "false" → enabled
		{"yes", true},      // ditto → enabled
	}
	for _, c := range cases {
		t.Run("env="+c.envValue, func(t *testing.T) {
			t.Setenv("M4_CLIENTS_ENABLED", c.envValue)
			srv, fx := newTestServer(t)
			resp := rawRequest(t, srv, "GET", "/api/clients", fx.lead1, nil)
			defer resp.Body.Close()
			if c.enabled && resp.StatusCode != 200 {
				body, _ := io.ReadAll(resp.Body)
				t.Errorf("env=%q expected enabled (200); got %d; body=%s",
					c.envValue, resp.StatusCode, body)
			}
			if !c.enabled && resp.StatusCode != 404 {
				body, _ := io.ReadAll(resp.Body)
				t.Errorf("env=%q expected kill-switch (404); got %d; body=%s",
					c.envValue, resp.StatusCode, body)
			}
		})
	}
}

// TestM4Clients_CreateClient_HappyPath: with flag on, lead can
// create a client + primary contact in one call. Server returns
// both ids; subsequent ListClients includes the new row.
func TestM4Clients_CreateClient_HappyPath(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)

	body := []byte(`{
		"name": "APSM",
		"primaryContactName": "Tyson",
		"primaryContactTitle": "Director of Sales / Co-owner"
	}`)
	resp := rawRequest(t, srv, "POST", "/api/clients", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST: status %d, body=%s", resp.StatusCode, buf)
	}
	var created struct {
		OrgID     string `json:"orgId"`
		ContactID string `json:"contactId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.OrgID == "" || created.ContactID == "" {
		t.Errorf("response: orgId=%q contactId=%q (both should be non-empty)", created.OrgID, created.ContactID)
	}

	// List should include the new row.
	listResp := rawRequest(t, srv, "GET", "/api/clients", fx.lead1, nil)
	defer listResp.Body.Close()
	if listResp.StatusCode != 200 {
		t.Fatalf("list: status %d", listResp.StatusCode)
	}
	var list struct {
		Clients []struct {
			Org struct {
				ID, Name string
			}
			PrimaryContact *struct {
				Name string
			}
		} `json:"clients"`
	}
	if err := json.NewDecoder(listResp.Body).Decode(&list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	var found bool
	for _, c := range list.Clients {
		if c.Org.ID == created.OrgID {
			found = true
			if c.Org.Name != "APSM" {
				t.Errorf("name: got %q", c.Org.Name)
			}
			if c.PrimaryContact == nil || c.PrimaryContact.Name != "Tyson" {
				t.Errorf("primary contact: got %+v", c.PrimaryContact)
			}
		}
	}
	if !found {
		t.Errorf("just-created client not in list response")
	}
}

// TestM4Clients_CreateDraftOffer_ServerComputesTotal: A5/A6
// binding — the server computes original_total_cents from
// hc × rate. The client cannot pre-bind a forged total.
//
// Pre-PR-C this test demonstrated server-side computation by
// sending a bogus `originalTotalCents: 999999` and asserting
// the response carried the server-computed 156000 (the
// extra field was silently dropped by the default decoder).
// Post-PR-C `decodeJSON` rejects the unknown field at HTTP 400
// before any binding happens — strictly stronger guarantee.
//
// The test now covers BOTH halves of the binding:
//
//  1. A request carrying originalTotalCents is rejected at
//     decode time (400 invalid_input).
//  2. A request without originalTotalCents succeeds and the
//     response carries the server-computed 156000 = 26 × 6000.
func TestM4Clients_CreateDraftOffer_ServerComputesTotal(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	// Create org + contact.
	orgID, contactID := createClientAPI(t, srv, fx.lead1, "APSM-test", "Tyson")
	// Create event.
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "APSM 2025 Offsite", "Nov 2025")

	// (1) Bogus originalTotalCents is rejected at decode time —
	// PR C invariant. Pre-PR-C this body would have succeeded
	// with the server silently dropping the unknown field.
	bogusBody := []byte(`{
		"clientContactId": "` + contactID + `",
		"planType": "concierge_plus",
		"estimatedHeadcount": 26,
		"ratePerPersonCents": 6000,
		"currency": "USD",
		"notes": "Includes venue scout, vendor coordination, day-of management.",
		"originalTotalCents": 999999
	}`)
	rejResp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/offers", fx.lead1, bogusBody)
	if rejResp.StatusCode != 400 {
		buf, _ := io.ReadAll(rejResp.Body)
		rejResp.Body.Close()
		t.Fatalf("originalTotalCents should be rejected as unknown field: status %d body=%s", rejResp.StatusCode, buf)
	}
	rejResp.Body.Close()

	// (2) Clean request without originalTotalCents — server
	// computes 26 × 6000 = 156000 and returns it.
	body := []byte(`{
		"clientContactId": "` + contactID + `",
		"planType": "concierge_plus",
		"estimatedHeadcount": 26,
		"ratePerPersonCents": 6000,
		"currency": "USD",
		"notes": "Includes venue scout, vendor coordination, day-of management."
	}`)
	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/offers", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("create offer: status %d body=%s", resp.StatusCode, buf)
	}
	var created struct {
		OfferID            string `json:"offerId"`
		OriginalTotalCents int    `json:"originalTotalCents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.OriginalTotalCents != 156000 {
		t.Errorf("A5/A6 binding: server should compute total; got %d, want 156000 (26 × 6000)",
			created.OriginalTotalCents)
	}
	// Read back via GET /api/events/{id} — the persisted value
	// matches the server's computation, not the client's bogus
	// 999999.
	detailResp := rawRequest(t, srv, "GET", "/api/events/"+eventID, fx.lead1, nil)
	defer detailResp.Body.Close()
	var detail struct {
		Offers []struct {
			OriginalTotalCents int    `json:"originalTotalCents"`
			Status             string `json:"status"`
		} `json:"offers"`
	}
	if err := json.NewDecoder(detailResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(detail.Offers) != 1 {
		t.Fatalf("offers: got %d, want 1", len(detail.Offers))
	}
	if detail.Offers[0].OriginalTotalCents != 156000 {
		t.Errorf("persisted total: got %d, want 156000", detail.Offers[0].OriginalTotalCents)
	}
	if detail.Offers[0].Status != "draft" {
		t.Errorf("status: got %q, want draft", detail.Offers[0].Status)
	}
}

// TestM4Clients_CreateDraftOffer_RejectsBadMath: A5 — server
// returns 400 with invalid_input on overflow.
func TestM4Clients_CreateDraftOffer_RejectsBadMath(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, contactID := createClientAPI(t, srv, fx.lead1, "OverflowCo", "Manager")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "BigEvent", "TBD")
	body := []byte(`{
		"clientContactId": "` + contactID + `",
		"planType": "concierge",
		"estimatedHeadcount": 100000,
		"ratePerPersonCents": 100000
	}`)
	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/offers", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		buf, _ := io.ReadAll(resp.Body)
		t.Errorf("overflow: status %d, want 400; body=%s", resp.StatusCode, buf)
	}
}

// TestM4Clients_CrossLead_ReadEventReturns404: A9 — lead L2
// cannot read lead L1's event detail. Uniform 404, no oracle.
func TestM4Clients_CrossLead_ReadEventReturns404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	// L1 creates a client + event.
	orgID, _ := createClientAPI(t, srv, fx.lead1, "L1-PrivateClient", "")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "L1-PrivateEvent", "TBD")
	// L2 tries to read.
	resp := rawRequest(t, srv, "GET", "/api/events/"+eventID, fx.lead2, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("cross-lead event read: status %d, want 404", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"code":"not_found"`) {
		t.Errorf("uniform 404 shape: body=%s", body)
	}
}

// TestM4Clients_UnauthenticatedDenied: outside the auth chain →
// 401, not 404. Auth fires before the flag gate.
func TestM4Clients_UnauthenticatedDenied(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, _ := newTestServer(t)
	resp := rawRequest(t, srv, "GET", "/api/clients", uuid.Nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("unauthenticated: status %d, want 401", resp.StatusCode)
	}
}

// ---- helpers ----

func createClientAPI(t *testing.T, srv *httptest.Server, actor uuid.UUID, name, primaryContact string) (orgID, contactID string) {
	t.Helper()
	bodyMap := map[string]string{"name": name}
	if primaryContact != "" {
		bodyMap["primaryContactName"] = primaryContact
	}
	body, _ := json.Marshal(bodyMap)
	resp := rawRequest(t, srv, "POST", "/api/clients", actor, body)
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("createClientAPI: status %d body=%s", resp.StatusCode, buf)
	}
	var created struct {
		OrgID     string `json:"orgId"`
		ContactID string `json:"contactId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("createClientAPI decode: %v", err)
	}
	return created.OrgID, created.ContactID
}

func createEventAPI(t *testing.T, srv *httptest.Server, actor uuid.UUID, orgID, name, timing string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": name, "timingText": timing})
	resp := rawRequest(t, srv, "POST", "/api/clients/"+orgID+"/events", actor, body)
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("createEventAPI: status %d body=%s", resp.StatusCode, buf)
	}
	var created struct {
		EventID string `json:"eventId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("createEventAPI decode: %v", err)
	}
	return created.EventID
}

// ---- M4.3 commit E — assignment + contractor read HTTP tests ----

// TestM4Clients_AssignContractor_HappyPath: lead assigns one of
// their own contractors. 201 with assignedAt; subsequent
// GET /api/events/{id} carries the assignment row.
func TestM4Clients_AssignContractor_HappyPath(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, _ := createClientAPI(t, srv, fx.lead1, "AssignHTTPCo", "Tyson")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "AssignHTTPEvt", "Nov 2025")

	body, _ := json.Marshal(map[string]string{
		"contractorId": fx.contractorA.String(),
		"roleLabel":    "Lead facilitator",
	})
	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/assignments", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("assign: status %d body=%s", resp.StatusCode, buf)
	}
	var assigned struct {
		EventID      string `json:"eventId"`
		ContractorID string `json:"contractorId"`
		AssignedAt   string `json:"assignedAt"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&assigned); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if assigned.ContractorID != fx.contractorA.String() {
		t.Errorf("contractor id round-trip: got %q", assigned.ContractorID)
	}
	if assigned.AssignedAt == "" {
		t.Error("assignedAt should be populated")
	}

	// Detail read includes the assignment.
	detailResp := rawRequest(t, srv, "GET", "/api/events/"+eventID, fx.lead1, nil)
	defer detailResp.Body.Close()
	var detail struct {
		Assignments []struct {
			ContractorID   string `json:"contractorId"`
			ContractorName string `json:"contractorName"`
			RoleLabel      string `json:"roleLabel"`
		} `json:"assignments"`
	}
	if err := json.NewDecoder(detailResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(detail.Assignments) != 1 {
		t.Fatalf("assignments: got %d, want 1", len(detail.Assignments))
	}
	if detail.Assignments[0].ContractorID != fx.contractorA.String() {
		t.Errorf("assignment contractor: got %q", detail.Assignments[0].ContractorID)
	}
	if detail.Assignments[0].RoleLabel != "Lead facilitator" {
		t.Errorf("role label: got %q", detail.Assignments[0].RoleLabel)
	}
}

// TestM4Clients_AssignContractor_Idempotent (DATA-002): a repeat POST
// for an already-active (event, contractor) returns 201 with the SAME
// assignedAt (the Doc 3 repeat-201 contract), and event detail shows
// exactly one assignment with the original role label preserved.
func TestM4Clients_AssignContractor_Idempotent(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, _ := createClientAPI(t, srv, fx.lead1, "IdemHTTPCo", "Tyson")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "IdemHTTPEvt", "Nov 2025")

	post := func(role string) string {
		body, _ := json.Marshal(map[string]string{
			"contractorId": fx.contractorA.String(),
			"roleLabel":    role,
		})
		resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/assignments", fx.lead1, body)
		defer resp.Body.Close()
		if resp.StatusCode != 201 {
			buf, _ := io.ReadAll(resp.Body)
			t.Fatalf("assign(%q): status %d body=%s", role, resp.StatusCode, buf)
		}
		var a struct {
			AssignedAt string `json:"assignedAt"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return a.AssignedAt
	}

	first := post("Lead facilitator")
	second := post("Note-taker") // repeat with a different label — must be idempotent
	if second != first {
		t.Errorf("repeat POST should return the existing assignedAt %q, got %q", first, second)
	}

	detailResp := rawRequest(t, srv, "GET", "/api/events/"+eventID, fx.lead1, nil)
	defer detailResp.Body.Close()
	var detail struct {
		Assignments []struct {
			ContractorID string `json:"contractorId"`
			RoleLabel    string `json:"roleLabel"`
		} `json:"assignments"`
	}
	if err := json.NewDecoder(detailResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(detail.Assignments) != 1 {
		t.Fatalf("expected exactly 1 assignment after a repeat POST, got %d", len(detail.Assignments))
	}
	if detail.Assignments[0].RoleLabel != "Lead facilitator" {
		t.Errorf("role label should be preserved from the first POST, got %q", detail.Assignments[0].RoleLabel)
	}
}

// TestM4Clients_AssignContractor_CrossStewardship_404: L1 tries
// to assign contractor C (whom L2 leads). 404 uniform.
func TestM4Clients_AssignContractor_CrossStewardship_404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, _ := createClientAPI(t, srv, fx.lead1, "CrossStewardHTTPCo", "")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "Evt", "TBD")

	body, _ := json.Marshal(map[string]string{"contractorId": fx.contractorC.String()})
	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/assignments", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		buf, _ := io.ReadAll(resp.Body)
		t.Errorf("cross-stewardship: status %d, want 404; body=%s", resp.StatusCode, buf)
	}
	got, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(got), `"code":"not_found"`) {
		t.Errorf("uniform 404 shape: body=%s", got)
	}
}

// TestM4Clients_AssignContractor_CrossLeadEvent_404: L1 tries to
// assign their contractor (A) to L2's event. 404 uniform.
func TestM4Clients_AssignContractor_CrossLeadEvent_404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, _ := createClientAPI(t, srv, fx.lead2, "L2EventCo", "")
	eventID := createEventAPI(t, srv, fx.lead2, orgID, "L2Evt", "TBD")

	body, _ := json.Marshal(map[string]string{"contractorId": fx.contractorA.String()})
	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/assignments", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		buf, _ := io.ReadAll(resp.Body)
		t.Errorf("cross-lead event: status %d, want 404; body=%s", resp.StatusCode, buf)
	}
}

// TestM4Clients_ContractorList_RoleGate_404: a LEAD hitting the
// contractor list endpoint gets 404 — the surface is private to
// contractors.
func TestM4Clients_ContractorList_RoleGate_404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	resp := rawRequest(t, srv, "GET", "/api/me/client-events", fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("lead on contractor list: status %d, want 404", resp.StatusCode)
	}
}

// TestM4Clients_ContractorList_Empty: contractor with no
// assignments gets 200 + empty events array.
func TestM4Clients_ContractorList_Empty(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	resp := rawRequest(t, srv, "GET", "/api/me/client-events", fx.contractorA, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("contractor list: status %d body=%s", resp.StatusCode, buf)
	}
	var got struct {
		Events []any `json:"events"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Events == nil {
		t.Errorf("events should be empty array not null")
	}
	if len(got.Events) != 0 {
		t.Errorf("contractor with no assignments: got %d events, want 0", len(got.Events))
	}
}

// TestM4Clients_ContractorDetail_EndToEnd: lead creates +
// sends offer + assigns; contractor reads the detail.
// Asserts:
//   - 200 OK
//   - commercial fields match (originalTotal=156000)
//   - signed delta = 0 (E)
//   - ledgerEntries is empty array (E)
//   - contact object exists with name + title but no email field
func TestM4Clients_ContractorDetail_EndToEnd(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, contactID := createClientAPI(t, srv, fx.lead1, "E2ECo", "Tyson")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "E2EEvt", "Nov 2025")
	offerID := createDraftOfferAPI(t, srv, fx.lead1, eventID, contactID, 26, 6000)
	// Send the offer.
	if r := rawRequest(t, srv, "POST",
		"/api/events/"+eventID+"/offers/"+offerID+"/send", fx.lead1, nil); r.StatusCode != 200 {
		buf, _ := io.ReadAll(r.Body)
		r.Body.Close()
		t.Fatalf("send: status %d body=%s", r.StatusCode, buf)
	}
	// Assign A.
	assignBody, _ := json.Marshal(map[string]string{"contractorId": fx.contractorA.String()})
	if r := rawRequest(t, srv, "POST",
		"/api/events/"+eventID+"/assignments", fx.lead1, assignBody); r.StatusCode != 201 {
		buf, _ := io.ReadAll(r.Body)
		r.Body.Close()
		t.Fatalf("assign: status %d body=%s", r.StatusCode, buf)
	}

	// Contractor reads detail.
	resp := rawRequest(t, srv, "GET",
		"/api/me/client-events/"+eventID, fx.contractorA, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("contractor detail: status %d body=%s", resp.StatusCode, buf)
	}
	var detail struct {
		Event struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"event"`
		OrgName string `json:"orgName"`
		Contact *struct {
			Name  string `json:"name"`
			Title string `json:"title"`
			// We pin the absence of an Email field below.
		} `json:"contact"`
		Offer struct {
			Status             string `json:"status"`
			PlanType           string `json:"planType"`
			EstimatedHeadcount int    `json:"estimatedHeadcount"`
			RatePerPersonCents int    `json:"ratePerPersonCents"`
			OriginalTotalCents int    `json:"originalTotalCents"`
		} `json:"offer"`
		OriginalTotalCents  int   `json:"originalTotalCents"`
		ProjectedTotalCents int   `json:"projectedTotalCents"`
		SignedDeltaCents    int   `json:"signedDeltaCents"`
		LedgerEntries       []any `json:"ledgerEntries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if detail.Event.ID != eventID {
		t.Errorf("event id: got %q", detail.Event.ID)
	}
	if detail.Offer.Status != "sent" {
		t.Errorf("offer status: got %q, want sent", detail.Offer.Status)
	}
	if detail.OriginalTotalCents != 156000 || detail.Offer.OriginalTotalCents != 156000 {
		t.Errorf("totals: got original=%d offer.original=%d, want 156000 each",
			detail.OriginalTotalCents, detail.Offer.OriginalTotalCents)
	}
	if detail.ProjectedTotalCents != 156000 {
		t.Errorf("projected total: got %d, want 156000 (E binding: == original)", detail.ProjectedTotalCents)
	}
	if detail.SignedDeltaCents != 0 {
		t.Errorf("signed delta: got %d, want 0 (E binding)", detail.SignedDeltaCents)
	}
	if detail.LedgerEntries == nil {
		t.Errorf("ledger entries should be empty array not null")
	}
	if len(detail.LedgerEntries) != 0 {
		t.Errorf("ledger entries: got %d, want 0 (E binding: F populates)", len(detail.LedgerEntries))
	}
	if detail.Contact == nil {
		t.Fatal("contact should be present")
	}
	if detail.Contact.Name != "Tyson" {
		t.Errorf("contact name: got %q", detail.Contact.Name)
	}

	// Pin A10: the contractor response body must NOT contain
	// "email" anywhere. Read the raw response again to scan.
	rawResp := rawRequest(t, srv, "GET",
		"/api/me/client-events/"+eventID, fx.contractorA, nil)
	defer rawResp.Body.Close()
	rawBody, _ := io.ReadAll(rawResp.Body)
	if strings.Contains(string(rawBody), `"email"`) {
		t.Errorf("A10 binding: contractor response leaked email; body=%s", rawBody)
	}
}

// TestM4Clients_ContractorDetail_Unassigned_404: contractor B
// tries to read an event L1 set up for A. Uniform 404.
func TestM4Clients_ContractorDetail_Unassigned_404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, contactID := createClientAPI(t, srv, fx.lead1, "OnlyForACo", "Tyson")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "OnlyForAEvt", "Nov 2025")
	offerID := createDraftOfferAPI(t, srv, fx.lead1, eventID, contactID, 10, 5000)
	if r := rawRequest(t, srv, "POST",
		"/api/events/"+eventID+"/offers/"+offerID+"/send", fx.lead1, nil); r.StatusCode != 200 {
		r.Body.Close()
		t.Fatalf("send: status %d", r.StatusCode)
	}
	// Assign only A.
	assignBody, _ := json.Marshal(map[string]string{"contractorId": fx.contractorA.String()})
	rawRequest(t, srv, "POST", "/api/events/"+eventID+"/assignments", fx.lead1, assignBody).Body.Close()

	// B (also under L1) tries to read.
	resp := rawRequest(t, srv, "GET",
		"/api/me/client-events/"+eventID, fx.contractorB, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("unassigned contractor read: status %d, want 404", resp.StatusCode)
	}
}

// TestM4Clients_ContractorDetail_LeadAccess_404: a lead hitting
// the contractor-event-detail endpoint gets 404 — same surface-
// privacy as the list.
func TestM4Clients_ContractorDetail_LeadAccess_404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	resp := rawRequest(t, srv, "GET",
		"/api/me/client-events/"+uuid.New().String(), fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("lead on contractor detail: status %d, want 404", resp.StatusCode)
	}
}

func createDraftOfferAPI(t *testing.T, srv *httptest.Server, actor uuid.UUID, eventID, contactID string, hc, rate int) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"clientContactId":    contactID,
		"planType":           "concierge_plus",
		"estimatedHeadcount": hc,
		"ratePerPersonCents": rate,
	})
	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/offers", actor, body)
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("createDraftOfferAPI: status %d body=%s", resp.StatusCode, buf)
	}
	var created struct {
		OfferID string `json:"offerId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("createDraftOfferAPI decode: %v", err)
	}
	return created.OfferID
}

// ---- M4.3 commit D — Send offer over HTTP ----

// TestM4Clients_SendOffer_HappyPath: lead sends own draft offer
// over the HTTP layer; response carries the refreshed offer view
// with status="sent" and a non-empty sentAt. Subsequent GET of
// the event detail reflects the same state.
func TestM4Clients_SendOffer_HappyPath(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, contactID := createClientAPI(t, srv, fx.lead1, "SendCo", "Tyson")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "SendEvt", "Nov 2025")
	offerID := createDraftOfferAPI(t, srv, fx.lead1, eventID, contactID, 26, 6000)

	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/offers/"+offerID+"/send", fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("send: status %d body=%s", resp.StatusCode, buf)
	}
	var sent struct {
		Offer struct {
			ID     string  `json:"id"`
			Status string  `json:"status"`
			SentAt *string `json:"sentAt"`
		} `json:"offer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sent); err != nil {
		t.Fatalf("decode send response: %v", err)
	}
	if sent.Offer.ID != offerID {
		t.Errorf("offer id round-trip: got %q, want %q", sent.Offer.ID, offerID)
	}
	if sent.Offer.Status != "sent" {
		t.Errorf("status: got %q, want sent", sent.Offer.Status)
	}
	if sent.Offer.SentAt == nil || *sent.Offer.SentAt == "" {
		t.Errorf("sentAt: got nil/empty, want timestamp")
	}
}

// TestM4Clients_SendOffer_DoubleSend_409_OFFER_FROZEN: second
// send returns 409 with the design-bound machine code OFFER_FROZEN.
// The envelope shape is the canonical APIError {code, message}.
func TestM4Clients_SendOffer_DoubleSend_409_OFFER_FROZEN(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, contactID := createClientAPI(t, srv, fx.lead1, "DoubleSendHTTPCo", "Tyson")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "Evt", "TBD")
	offerID := createDraftOfferAPI(t, srv, fx.lead1, eventID, contactID, 12, 5500)

	if r := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/offers/"+offerID+"/send", fx.lead1, nil); r.StatusCode != 200 {
		buf, _ := io.ReadAll(r.Body)
		r.Body.Close()
		t.Fatalf("first send status %d body=%s", r.StatusCode, buf)
	}
	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/offers/"+offerID+"/send", fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 409 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("double-send: status %d, want 409 (OFFER_FROZEN); body=%s", resp.StatusCode, buf)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"code":"OFFER_FROZEN"`) {
		t.Errorf("body should carry code=OFFER_FROZEN; got %s", body)
	}
	// Message is human-facing; pin its shape so accidental copy
	// changes break the tripwire.
	if !strings.Contains(string(body), `"message":`) {
		t.Errorf("body should carry a message field; got %s", body)
	}
}

// TestM4Clients_SendOffer_CrossLead_404: lead 2 cannot see lead
// 1's draft, so the send attempt collapses to uniform 404 — not
// 409. Critical so the 409 code can never leak as an oracle.
func TestM4Clients_SendOffer_CrossLead_404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	orgID, contactID := createClientAPI(t, srv, fx.lead1, "CrossSendHTTPCo", "Tyson")
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "PrivateEvt", "TBD")
	offerID := createDraftOfferAPI(t, srv, fx.lead1, eventID, contactID, 8, 5000)

	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/offers/"+offerID+"/send", fx.lead2, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		buf, _ := io.ReadAll(resp.Body)
		t.Errorf("cross-lead send: status %d, want 404; body=%s", resp.StatusCode, buf)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"code":"not_found"`) {
		t.Errorf("uniform 404 shape: body=%s", body)
	}
	// Must NOT leak the 409 code on cross-lead. If it did, an
	// outsider could probe the offer-id space for valid rows by
	// looking for 409 vs 404 responses.
	if strings.Contains(string(body), "OFFER_FROZEN") {
		t.Errorf("cross-lead body leaked OFFER_FROZEN oracle: %s", body)
	}
}

// TestM4Clients_SendOffer_KillSwitchDisables_404: with the
// emergency kill switch on (`M4_CLIENTS_ENABLED=false`), the
// send-offer route returns the uniform 404 envelope, same as
// every other M4.3 route. Redundant with the kill-switch
// tripwire above; pinned here as a unit test so a future
// refactor that re-orders flag/auth/handler stays honest.
func TestM4Clients_SendOffer_KillSwitchDisables_404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "false")
	srv, fx := newTestServer(t)
	resp := rawRequest(t, srv, "POST",
		"/api/events/"+uuid.New().String()+"/offers/"+uuid.New().String()+"/send",
		fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("kill-switch send: status %d, want 404", resp.StatusCode)
	}
}

// ---- M4.3 commit F — append ledger + invoice helper HTTP ----

// setupSentAPSMHTTP creates an APSM-shaped event with a sent
// offer (Concierge Plus, 26 × $60 = $1,560) and returns the
// IDs the F HTTP tests need. Shared so each test stays focused
// on the API behaviour, not fixture wrangling.
func setupSentAPSMHTTP(t *testing.T, srv *httptest.Server, lead uuid.UUID) (orgID, eventID, offerID string) {
	t.Helper()
	o, c := createClientAPI(t, srv, lead, "APSM-F-HTTP", "Tyson")
	ev := createEventAPI(t, srv, lead, o, "APSM 2025 Offsite", "Nov 2025")
	off := createDraftOfferAPI(t, srv, lead, ev, c, 26, 6000)
	if r := rawRequest(t, srv, "POST",
		"/api/events/"+ev+"/offers/"+off+"/send", lead, nil); r.StatusCode != 200 {
		buf, _ := io.ReadAll(r.Body)
		r.Body.Close()
		t.Fatalf("setup send: status %d body=%s", r.StatusCode, buf)
	}
	return o, ev, off
}

// TestM4Clients_AppendLedger_HappyPath: lead appends estimated
// headcount 30 → 201 with the new entry + post-state invoice
// helper. APSM 26 → 30 produces:
//   - originalTotalCents = 156000
//   - projectedTotalCents = 180000
//   - signedDeltaCents = 24000 (+$240)
//   - currentHeadcountSource = "ledger"
//
// Subsequent GET /api/events/{id} reflects the same numbers.
func TestM4Clients_AppendLedger_HappyPath(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	_, eventID, _ := setupSentAPSMHTTP(t, srv, fx.lead1)

	body, _ := json.Marshal(map[string]string{
		"field":    "estimated_headcount",
		"newValue": "30",
		"reason":   "client added 4 more delegates",
	})
	resp := rawRequest(t, srv, "POST", "/api/events/"+eventID+"/ledger", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("append: status %d body=%s", resp.StatusCode, buf)
	}
	var out struct {
		Entry struct {
			ID         string `json:"id"`
			Field      string `json:"field"`
			OldValue   string `json:"oldValue"`
			NewValue   string `json:"newValue"`
			Reason     string `json:"reason"`
			AuthorName string `json:"authorName"`
		} `json:"entry"`
		Invoice struct {
			OriginalTotalCents     int    `json:"originalTotalCents"`
			ProjectedTotalCents    int    `json:"projectedTotalCents"`
			SignedDeltaCents       int    `json:"signedDeltaCents"`
			CurrentHeadcountValue  int    `json:"currentHeadcountValue"`
			CurrentHeadcountSource string `json:"currentHeadcountSource"`
		} `json:"invoice"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Entry.Field != "estimated_headcount" {
		t.Errorf("field: got %q", out.Entry.Field)
	}
	if out.Entry.OldValue != "26" {
		t.Errorf("old value: got %q, want 26 (snapshot fallback)", out.Entry.OldValue)
	}
	if out.Entry.NewValue != "30" {
		t.Errorf("new value: got %q", out.Entry.NewValue)
	}
	if out.Entry.Reason != "client added 4 more delegates" {
		t.Errorf("reason round-trip: got %q", out.Entry.Reason)
	}
	if out.Entry.AuthorName == "" {
		t.Error("authorName should be populated")
	}
	if out.Invoice.OriginalTotalCents != 156000 ||
		out.Invoice.ProjectedTotalCents != 180000 ||
		out.Invoice.SignedDeltaCents != 24000 {
		t.Errorf("APSM 26→30 fixture: got original=%d projected=%d delta=%d; want 156000/180000/24000",
			out.Invoice.OriginalTotalCents, out.Invoice.ProjectedTotalCents, out.Invoice.SignedDeltaCents)
	}
	if out.Invoice.CurrentHeadcountValue != 30 {
		t.Errorf("currentHeadcountValue: got %d, want 30", out.Invoice.CurrentHeadcountValue)
	}
	if out.Invoice.CurrentHeadcountSource != "ledger" {
		t.Errorf("currentHeadcountSource: got %q, want ledger", out.Invoice.CurrentHeadcountSource)
	}

	// Subsequent GET /api/events/{id} carries the same numbers.
	detailResp := rawRequest(t, srv, "GET", "/api/events/"+eventID, fx.lead1, nil)
	defer detailResp.Body.Close()
	var detail struct {
		LedgerEntries []struct {
			Field    string `json:"field"`
			NewValue string `json:"newValue"`
		} `json:"ledgerEntries"`
		Invoice struct {
			ProjectedTotalCents int    `json:"projectedTotalCents"`
			SignedDeltaCents    int    `json:"signedDeltaCents"`
			Source              string `json:"currentHeadcountSource"`
		} `json:"invoice"`
	}
	if err := json.NewDecoder(detailResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(detail.LedgerEntries) != 1 || detail.LedgerEntries[0].NewValue != "30" {
		t.Errorf("subsequent GET: ledger missing or wrong; got %+v", detail.LedgerEntries)
	}
	if detail.Invoice.ProjectedTotalCents != 180000 || detail.Invoice.SignedDeltaCents != 24000 {
		t.Errorf("subsequent GET: invoice math wrong; got projected=%d delta=%d",
			detail.Invoice.ProjectedTotalCents, detail.Invoice.SignedDeltaCents)
	}
	if detail.Invoice.Source != "ledger" {
		t.Errorf("subsequent GET source: got %q", detail.Invoice.Source)
	}
}

// TestM4Clients_AppendLedger_ContractorReadsLedger: contractor
// assigned to an event sees ledger entries the lead appended
// + the projected total / signed delta computed server-side.
// APSM 26→30 fixture appears in the contractor's response.
func TestM4Clients_AppendLedger_ContractorReadsLedger(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	_, eventID, _ := setupSentAPSMHTTP(t, srv, fx.lead1)

	// Assign contractor A.
	assignBody, _ := json.Marshal(map[string]string{"contractorId": fx.contractorA.String()})
	if r := rawRequest(t, srv, "POST",
		"/api/events/"+eventID+"/assignments", fx.lead1, assignBody); r.StatusCode != 201 {
		r.Body.Close()
		t.Fatalf("assign status %d", r.StatusCode)
	}
	// Lead appends headcount 30.
	body, _ := json.Marshal(map[string]string{"field": "estimated_headcount", "newValue": "30"})
	if r := rawRequest(t, srv, "POST",
		"/api/events/"+eventID+"/ledger", fx.lead1, body); r.StatusCode != 201 {
		r.Body.Close()
		t.Fatalf("append status %d", r.StatusCode)
	}

	// Contractor reads detail.
	resp := rawRequest(t, srv, "GET",
		"/api/me/client-events/"+eventID, fx.contractorA, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		buf, _ := io.ReadAll(resp.Body)
		t.Fatalf("contractor detail: status %d body=%s", resp.StatusCode, buf)
	}
	var detail struct {
		ProjectedTotalCents    int    `json:"projectedTotalCents"`
		SignedDeltaCents       int    `json:"signedDeltaCents"`
		CurrentHeadcountValue  int    `json:"currentHeadcountValue"`
		CurrentHeadcountSource string `json:"currentHeadcountSource"`
		LedgerEntries          []struct {
			Field    string `json:"field"`
			OldValue string `json:"oldValue"`
			NewValue string `json:"newValue"`
		} `json:"ledgerEntries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if detail.ProjectedTotalCents != 180000 || detail.SignedDeltaCents != 24000 {
		t.Errorf("contractor sees server-computed totals: got projected=%d delta=%d; want 180000/24000",
			detail.ProjectedTotalCents, detail.SignedDeltaCents)
	}
	if detail.CurrentHeadcountSource != "ledger" {
		t.Errorf("contractor source: got %q, want ledger", detail.CurrentHeadcountSource)
	}
	if len(detail.LedgerEntries) != 1 ||
		detail.LedgerEntries[0].Field != "estimated_headcount" ||
		detail.LedgerEntries[0].OldValue != "26" ||
		detail.LedgerEntries[0].NewValue != "30" {
		t.Errorf("contractor ledger: got %+v", detail.LedgerEntries)
	}
}

// TestM4Clients_AppendLedger_ContractorCannotAppend_404: a
// contractor hitting POST /api/events/{id}/ledger is rejected
// at the role gate before the audit boundary. Uniform 404.
func TestM4Clients_AppendLedger_ContractorCannotAppend_404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	_, eventID, _ := setupSentAPSMHTTP(t, srv, fx.lead1)
	// Assign A so the contractor can at least see the event.
	assignBody, _ := json.Marshal(map[string]string{"contractorId": fx.contractorA.String()})
	rawRequest(t, srv, "POST", "/api/events/"+eventID+"/assignments", fx.lead1, assignBody).Body.Close()

	body, _ := json.Marshal(map[string]string{"field": "estimated_headcount", "newValue": "30"})
	resp := rawRequest(t, srv, "POST",
		"/api/events/"+eventID+"/ledger", fx.contractorA, body)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		buf, _ := io.ReadAll(resp.Body)
		t.Errorf("contractor append: status %d, want 404; body=%s", resp.StatusCode, buf)
	}
}

// TestM4Clients_AppendLedger_CrossLead_404: L2 cannot append to
// L1's event. Uniform 404.
func TestM4Clients_AppendLedger_CrossLead_404(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	_, eventID, _ := setupSentAPSMHTTP(t, srv, fx.lead1)

	body, _ := json.Marshal(map[string]string{"field": "estimated_headcount", "newValue": "30"})
	resp := rawRequest(t, srv, "POST",
		"/api/events/"+eventID+"/ledger", fx.lead2, body)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("cross-lead append: status %d, want 404", resp.StatusCode)
	}
}

// TestM4Clients_AppendLedger_InvalidField_400: a field name
// outside the migration 026 enum is refused as invalid input.
func TestM4Clients_AppendLedger_InvalidField_400(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	_, eventID, _ := setupSentAPSMHTTP(t, srv, fx.lead1)

	body, _ := json.Marshal(map[string]string{"field": "made_up_field", "newValue": "x"})
	resp := rawRequest(t, srv, "POST",
		"/api/events/"+eventID+"/ledger", fx.lead1, body)
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("invalid field: status %d, want 400", resp.StatusCode)
	}
	got, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(got), `"code":"invalid_input"`) {
		t.Errorf("invalid_input envelope: body=%s", got)
	}
}
