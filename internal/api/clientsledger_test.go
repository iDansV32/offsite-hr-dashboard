package api_test

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestM4Clients_FlagGate_DarkByDefault: every M4.3 route returns
// uniform 404 when M4_CLIENTS_ENABLED is unset (the default in
// test). A1 binding — schema may exist; product surface stays
// dark.
func TestM4Clients_FlagGate_DarkByDefault(t *testing.T) {
	srv, fx := newTestServer(t)
	id := uuid.New().String()
	routes := []struct {
		method, path string
		body         string
	}{
		{"GET", "/api/clients", ""},
		{"POST", "/api/clients", `{"name":"x"}`},
		{"GET", "/api/clients/" + id, ""},
		{"POST", "/api/clients/" + id + "/contacts", `{"name":"x"}`},
		{"POST", "/api/clients/" + id + "/events", `{"name":"e","timingText":"t"}`},
		{"GET", "/api/events/" + id, ""},
		{"POST", "/api/events/" + id + "/offers", `{}`},
		// Commit D — send-offer route also gated by the same flag.
		{"POST", "/api/events/" + id + "/offers/" + uuid.New().String() + "/send", ""},
	}
	for _, r := range routes {
		t.Run(r.method+r.path, func(t *testing.T) {
			var body []byte
			if r.body != "" {
				body = []byte(r.body)
			}
			resp := rawRequest(t, srv, r.method, r.path, fx.lead1, body)
			defer resp.Body.Close()
			if resp.StatusCode != 404 {
				t.Errorf("flag off, %s %s: got status %d, want 404", r.method, r.path, resp.StatusCode)
			}
			data, _ := io.ReadAll(resp.Body)
			if !strings.Contains(string(data), `"code":"not_found"`) {
				t.Errorf("flag off, %s %s: body=%s (want uniform not_found shape)", r.method, r.path, data)
			}
		})
	}
}

// TestM4Clients_FlagGate_EnabledLetsThrough: when the flag is
// set to "true", at least the read paths succeed (with empty
// results since no clients exist for fresh fixture leads).
// We don't deep-test functionality here — that's the service
// test's job. We pin the gate's enable shape only.
func TestM4Clients_FlagGate_EnabledLetsThrough(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	resp := rawRequest(t, srv, "GET", "/api/clients", fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("flag on, GET /api/clients: got status %d, body=%s", resp.StatusCode, body)
	}
	var got struct {
		Clients []any `json:"clients"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Clients == nil {
		t.Errorf("clients should be empty array not null; got nil")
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
// hc × rate. The client can preview but the response carries
// the server-side value.
func TestM4Clients_CreateDraftOffer_ServerComputesTotal(t *testing.T) {
	t.Setenv("M4_CLIENTS_ENABLED", "true")
	srv, fx := newTestServer(t)
	// Create org + contact.
	orgID, contactID := createClientAPI(t, srv, fx.lead1, "APSM-test", "Tyson")
	// Create event.
	eventID := createEventAPI(t, srv, fx.lead1, orgID, "APSM 2025 Offsite", "Nov 2025")
	// Create draft offer — 26 × 6000 = 156000. The client could
	// have sent a totally bogus originalTotalCents in its request
	// (we don't accept that field in the request shape — verified
	// here by sending one and seeing the response carry the
	// server-side value).
	body := []byte(`{
		"clientContactId": "` + contactID + `",
		"planType": "concierge_plus",
		"estimatedHeadcount": 26,
		"ratePerPersonCents": 6000,
		"currency": "USD",
		"notes": "Includes venue scout, vendor coordination, day-of management.",
		"originalTotalCents": 999999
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

// TestM4Clients_SendOffer_FlagOff_404: redundant with the dark
// tripwire above, but pinned here as a unit test so a future
// refactor that re-orders flag/auth/handler stays honest.
func TestM4Clients_SendOffer_FlagOff_404(t *testing.T) {
	// No t.Setenv — flag stays off.
	srv, fx := newTestServer(t)
	resp := rawRequest(t, srv, "POST",
		"/api/events/"+uuid.New().String()+"/offers/"+uuid.New().String()+"/send",
		fx.lead1, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("flag-off send: status %d, want 404", resp.StatusCode)
	}
}
